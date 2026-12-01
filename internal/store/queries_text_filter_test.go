package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func textQuery(t *testing.T, ctx context.Context, s *Store, conn uuid.UUID, sqlText string, dur float64) uuid.UUID {
	t.Helper()

	q, err := s.CreateQuery(ctx, &Query{
		ConnectionID: conn,
		SQLText:      sqlText,
		ExecutedAt:   time.Now(),
		DurationMs:   &dur,
	})
	require.NoError(t, err)

	return q.UID
}

func TestListQueriesTextFilter(t *testing.T) {
	t.Parallel()

	s := setupTestStore(t)
	ctx := context.Background()
	user, db := createTestUserAndDatabase(t, ctx, s, "qtext")

	conn, err := s.CreateConnection(ctx, user.UID, db.UID, "10.9.9.6")
	require.NoError(t, err)

	other, err := s.CreateConnection(ctx, user.UID, db.UID, "10.9.9.5")
	require.NoError(t, err)

	users := textQuery(t, ctx, s, conn.UID, "SELECT * FROM users", 5)
	orders := textQuery(t, ctx, s, conn.UID, "SELECT * FROM orders WHERE discount = '50%'", 40)
	underscore := textQuery(t, ctx, s, conn.UID, "SELECT user_id FROM Users_Archive", 20)
	backslash := textQuery(t, ctx, s, conn.UID, `SELECT 'a\b'`, 1)
	otherUsers := textQuery(t, ctx, s, other.UID, "DELETE FROM users", 3)

	base := QueryFilter{UserID: &user.UID}

	cases := []struct {
		text string
		want []uuid.UUID
	}{
		{"FROM users", []uuid.UUID{otherUsers, underscore, users}},
		{"from USERS", []uuid.UUID{otherUsers, underscore, users}},
		{"no such statement", []uuid.UUID{}},
		{"50%", []uuid.UUID{orders}},
		{"%", []uuid.UUID{orders}}, // a wildcard would match every row
		{"r_i", []uuid.UUID{underscore}},
		{"_", []uuid.UUID{underscore}}, // idem
		{`a\b`, []uuid.UUID{backslash}},
		{"", []uuid.UUID{otherUsers, backslash, underscore, orders, users}},
	}

	for _, tc := range cases {
		f := base
		f.Text = tc.text
		assert.Equal(t, tc.want, queryUIDs(t, ctx, s, f), "q=%q", tc.text)
	}

	// AND-ed with another filter.
	f := base
	f.Text, f.ConnectionID = "users", &conn.UID
	assert.Equal(t, []uuid.UUID{underscore, users}, queryUIDs(t, ctx, s, f))

	// Composes with the duration sort.
	f = base
	f.Text, f.Sort, f.Order = "users", QuerySortDurationMs, SortDesc
	assert.Equal(t, []uuid.UUID{underscore, users, otherUsers}, queryUIDs(t, ctx, s, f))

	// And with the before cursor.
	f = base
	f.Text, f.BeforeUID = "users", &underscore
	assert.Equal(t, []uuid.UUID{users}, queryUIDs(t, ctx, s, f))
}

func TestEscapeLikePattern(t *testing.T) {
	t.Parallel()

	assert.Equal(t, `50\%`, escapeLikePattern("50%"))
	assert.Equal(t, `a\_b`, escapeLikePattern("a_b"))
	assert.Equal(t, `a\\b`, escapeLikePattern(`a\b`))
	assert.Equal(t, "plain", escapeLikePattern("plain"))
}
