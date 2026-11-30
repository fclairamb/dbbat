package mongodb

import (
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fclairamb/dbbat/internal/proxy/shared"
	"github.com/fclairamb/dbbat/internal/store"
)

// aliasSession is a session on a server row whose dbbat Name differs from its
// upstream DatabaseName.
func aliasSession() *Session {
	return &Session{database: &store.Server{Name: "orders", DatabaseName: "orders_prod"}}
}

// forwardedBody runs prepareForwarded on body and returns the command body of
// the forwarded message, plus whether the message was the client's own.
func forwardedBody(t *testing.T, s *Session, body bson.Raw, cmd string) (bson.Raw, bool) {
	t.Helper()

	m := opMsgMessage(t, body)

	parsed, err := parseOpMsg(m.body)
	if err != nil {
		t.Fatalf("parseOpMsg: %v", err)
	}

	forwarded, err := s.prepareForwarded(m, parsed, body, cmd)
	if err != nil {
		t.Fatalf("prepareForwarded: %v", err)
	}

	roundTripped, err := parseOpMsg(forwarded.body)
	if err != nil {
		t.Fatalf("parseOpMsg(forwarded): %v", err)
	}

	out, ok := roundTripped.commandBody()
	if !ok {
		t.Fatal("forwarded message has no command body")
	}

	return out, forwarded == m
}

func TestPrepareForwarded_AliasDBRewrittenToUpstream(t *testing.T) {
	t.Parallel()

	s := aliasSession()
	body := mustRaw(t, bson.D{
		{Key: "find", Value: "widgets"},
		{Key: "filter", Value: bson.D{{Key: "$db", Value: "orders"}}},
		{Key: "$db", Value: "orders"},
	})

	out, same := forwardedBody(t, s, body, "find")
	if same {
		t.Fatal("the alias was forwarded as it arrived")
	}

	if got, _ := out.Lookup("$db").StringValueOK(); got != "orders_prod" {
		t.Fatalf("$db = %q, want orders_prod", got)
	}

	// Only the command's own $db is a database name; a filter value is data.
	if got, _ := out.Lookup("filter", "$db").StringValueOK(); got != "orders" {
		t.Fatalf("filter.$db = %q, want it untouched", got)
	}

	if got, _ := out.Lookup("find").StringValueOK(); got != "widgets" {
		t.Fatalf("find = %q, want widgets", got)
	}

	// The command name must still be the first field.
	first, err := out.IndexErr(0)
	if err != nil || first.Key() != "find" {
		t.Fatalf("first field = %v (%v), want find", first, err)
	}
}

func TestPrepareForwarded_AliasStageTargetsRewritten(t *testing.T) {
	t.Parallel()

	s := aliasSession()
	ns := func(db string) bson.D { return bson.D{{Key: "db", Value: db}, {Key: "coll", Value: "x"}} }

	body := mustRaw(t, bson.D{
		{Key: "aggregate", Value: "widgets"},
		{Key: "pipeline", Value: bson.A{
			bson.D{{Key: "$lookup", Value: bson.D{
				{Key: "from", Value: ns("orders")},
				{Key: "as", Value: "l"},
				{Key: "pipeline", Value: bson.A{
					bson.D{{Key: "$unionWith", Value: bson.D{{Key: "coll", Value: ns("orders")}}}},
				}},
			}}},
			bson.D{{Key: "$facet", Value: bson.D{{Key: "f", Value: bson.A{
				bson.D{{Key: "$graphLookup", Value: bson.D{{Key: "from", Value: ns("orders")}}}},
			}}}}},
			bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: ns("orders")}}}},
		}},
		{Key: "cursor", Value: bson.D{}},
		{Key: "$db", Value: "orders_prod"},
	})

	out, _ := forwardedBody(t, s, body, "aggregate")

	for _, path := range [][]string{
		{"pipeline", "0", "$lookup", "from", "db"},
		{"pipeline", "0", "$lookup", "pipeline", "0", "$unionWith", "coll", "db"},
		{"pipeline", "1", "$facet", "f", "0", "$graphLookup", "from", "db"},
		{"pipeline", "2", "$merge", "into", "db"},
		{"$db"},
	} {
		if got, _ := out.Lookup(path...).StringValueOK(); got != "orders_prod" {
			t.Errorf("%v = %q, want orders_prod", path, got)
		}
	}

	if got, _ := out.Lookup("pipeline", "0", "$lookup", "as").StringValueOK(); got != "l" {
		t.Errorf("$lookup.as = %q, want l", got)
	}
}

func TestPrepareForwarded_AliasOutAndExplainRewritten(t *testing.T) {
	t.Parallel()

	s := aliasSession()
	body := mustRaw(t, bson.D{
		{Key: "explain", Value: bson.D{
			{Key: "aggregate", Value: "widgets"},
			{Key: "pipeline", Value: bson.A{
				bson.D{{Key: "$out", Value: bson.D{{Key: "db", Value: "orders"}, {Key: "coll", Value: "y"}}}},
			}},
		}},
		{Key: "$db", Value: "orders_prod"},
	})

	out, _ := forwardedBody(t, s, body, "explain")

	if got, _ := out.Lookup("explain", "pipeline", "0", "$out", "db").StringValueOK(); got != "orders_prod" {
		t.Fatalf("$out.db = %q, want orders_prod", got)
	}
}

func TestPrepareForwarded_NoAliasForwardedByteIdentical(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cmd  string
		body bson.D
	}{
		{"upstream name", "find", bson.D{{Key: "find", Value: "widgets"}, {Key: "$db", Value: "orders_prod"}}},
		{"admin diagnostic", "ping", bson.D{{Key: "ping", Value: int32(1)}, {Key: "$db", Value: "admin"}}},
		{"string-shorthand stages", "aggregate", bson.D{
			{Key: "aggregate", Value: "widgets"},
			{Key: "pipeline", Value: bson.A{
				bson.D{{Key: "$unionWith", Value: "orders"}},
				bson.D{{Key: "$out", Value: "orders"}},
			}},
			{Key: "$db", Value: "orders_prod"},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			body := mustRaw(t, tc.body)

			out, same := forwardedBody(t, aliasSession(), body, tc.cmd)
			if !same || !bytesEqual(out, body) {
				t.Fatalf("forwarded %v, want the client's bytes %v", out, body)
			}
		})
	}
}

func TestPrepareForwarded_SameNameRowUntouched(t *testing.T) {
	t.Parallel()

	s := &Session{database: &store.Server{Name: "orders", DatabaseName: "orders"}}
	body := mustRaw(t, bson.D{{Key: "find", Value: "widgets"}, {Key: "$db", Value: "orders"}})

	if _, same := forwardedBody(t, s, body, "find"); !same {
		t.Fatal("a row whose Name equals its DatabaseName had its command rewritten")
	}
}

// TestAliasRow_OtherDatabaseStillRefused: the rewrite runs after the check, and
// the check still refuses anything that is neither of the row's names.
func TestAliasRow_OtherDatabaseStillRefused(t *testing.T) {
	t.Parallel()

	row := aliasSession().database
	grant := &store.Grant{Definition: &store.GrantDefinition{}} // no controls: a full-write grant

	body := mustRaw(t, bson.D{{Key: "find", Value: "widgets"}, {Key: "$db", Value: "billing"}})
	if err := shared.ValidateMongoCommand("find", "billing", body, row, grant); !errors.Is(err, shared.ErrMongoDatabaseBlocked) {
		t.Fatalf("$db billing: err = %v, want ErrMongoDatabaseBlocked", err)
	}

	merge := mustRaw(t, bson.D{
		{Key: "aggregate", Value: "widgets"},
		{Key: "pipeline", Value: bson.A{
			bson.D{{Key: "$merge", Value: bson.D{{Key: "into", Value: bson.D{{Key: "db", Value: "billing"}, {Key: "coll", Value: "x"}}}}}},
		}},
		{Key: "$db", Value: "orders"},
	})
	if err := shared.ValidateMongoCommand("aggregate", "orders", merge, row, grant); !errors.Is(err, shared.ErrMongoDatabaseBlocked) {
		t.Fatalf("$merge into billing: err = %v, want ErrMongoDatabaseBlocked", err)
	}

	alias := mustRaw(t, bson.D{{Key: "find", Value: "widgets"}, {Key: "$db", Value: "orders"}})
	if err := shared.ValidateMongoCommand("find", "orders", alias, row, grant); err != nil {
		t.Fatalf("$db alias: err = %v, want allowed", err)
	}
}
