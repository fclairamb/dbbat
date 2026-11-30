package mongodb

import (
	"encoding/binary"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The $db check (shared.mongoDatabaseAllowed) accepts a command addressed to
// either name of the session's server row: its upstream DatabaseName, or its
// dbbat Name — the alias a client puts in its URI path. Accepting the alias is
// fine; forwarding it is not. mongod knows nothing of dbbat's names, so a
// `$db: "orders"` on a row whose upstream database is `orders_prod` would run
// against the database `orders` — one the grant never named — with the row's
// stored credentials, and be logged against the grant as if it had not.
//
// So the forwarded copy has every database name the check resolved through the
// alias rewritten to the row's DatabaseName: the message's own `$db`, and the
// `db` of a pipeline stage's {db, coll} namespace ($out, $merge.into,
// $lookup.from, $graphLookup.from, $unionWith.coll), nested pipelines and the
// command an `explain` wraps included — the same places the check looks.

// bsonTypeDocument and bsonTypeArray are the BSON element type bytes for an
// embedded document and an array.
const (
	bsonTypeDocument = 0x03
	bsonTypeArray    = 0x04
)

// dbAliasRewriter rewrites database names equal to alias into target.
type dbAliasRewriter struct {
	alias  string
	target string
}

// applyDBAlias returns the command body with the server row's alias rewritten
// to its upstream database name, and reports whether it changed.
func (s *Session) applyDBAlias(body bson.Raw) (bson.Raw, bool, error) {
	if s.database == nil {
		return body, false, nil
	}

	alias, target := s.database.Name, s.database.DatabaseName
	if alias == "" || target == "" || alias == target {
		return body, false, nil
	}

	return dbAliasRewriter{alias: alias, target: target}.command(body)
}

// command rewrites a command document: its `$db`, its `pipeline`, and the
// command an `explain` wraps.
func (r dbAliasRewriter) command(doc bson.Raw) (bson.Raw, bool, error) {
	return rewriteElements(doc, func(e bson.RawElement) ([]byte, bool, error) {
		switch e.Key() {
		case "$db":
			return r.dbName(e)
		case "pipeline":
			return rewriteNested(e, bsonTypeArray, r.pipeline)
		case "explain":
			return rewriteNested(e, bsonTypeDocument, r.command)
		}

		return nil, false, nil
	})
}

// pipeline rewrites each stage of one pipeline level.
func (r dbAliasRewriter) pipeline(arr bson.Raw) (bson.Raw, bool, error) {
	return rewriteElements(arr, func(e bson.RawElement) ([]byte, bool, error) {
		return rewriteNested(e, bsonTypeDocument, r.stage)
	})
}

// stage rewrites one pipeline stage document.
func (r dbAliasRewriter) stage(doc bson.Raw) (bson.Raw, bool, error) {
	return rewriteElements(doc, func(e bson.RawElement) ([]byte, bool, error) {
		switch e.Key() {
		case "$out":
			return rewriteNested(e, bsonTypeDocument, r.namespace)
		case "$merge":
			return rewriteNested(e, bsonTypeDocument, r.namespaceField("into"))
		case "$lookup", "$graphLookup":
			return rewriteNested(e, bsonTypeDocument, r.namespaceField("from"))
		case "$unionWith":
			return rewriteNested(e, bsonTypeDocument, r.namespaceField("coll"))
		case "$facet":
			return rewriteNested(e, bsonTypeDocument, r.facet)
		}

		return nil, false, nil
	})
}

// namespaceField rewrites a stage value whose namespace sits under field, and
// whose sub-pipeline (if any) sits under `pipeline`.
func (r dbAliasRewriter) namespaceField(field string) func(bson.Raw) (bson.Raw, bool, error) {
	return func(doc bson.Raw) (bson.Raw, bool, error) {
		return rewriteElements(doc, func(e bson.RawElement) ([]byte, bool, error) {
			switch e.Key() {
			case field:
				return rewriteNested(e, bsonTypeDocument, r.namespace)
			case "pipeline":
				return rewriteNested(e, bsonTypeArray, r.pipeline)
			}

			return nil, false, nil
		})
	}
}

// namespace rewrites the `db` of a {db, coll} document.
func (r dbAliasRewriter) namespace(doc bson.Raw) (bson.Raw, bool, error) {
	return rewriteElements(doc, func(e bson.RawElement) ([]byte, bool, error) {
		if e.Key() == "db" {
			return r.dbName(e)
		}

		return nil, false, nil
	})
}

// facet rewrites each of a $facet's named sub-pipelines.
func (r dbAliasRewriter) facet(doc bson.Raw) (bson.Raw, bool, error) {
	return rewriteElements(doc, func(e bson.RawElement) ([]byte, bool, error) {
		return rewriteNested(e, bsonTypeArray, r.pipeline)
	})
}

// dbName returns the element rewritten to the target when it is the string
// alias.
func (r dbAliasRewriter) dbName(e bson.RawElement) ([]byte, bool, error) {
	name, ok := e.Value().StringValueOK()
	if !ok || name != r.alias {
		return nil, false, nil
	}

	out := make([]byte, 0, len(e.Key())+len(r.target)+7)
	out = append(out, bsonTypeString)
	out = append(out, e.Key()...)
	out = append(out, 0)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.target)+1))
	out = append(out, r.target...)
	out = append(out, 0)

	return out, true, nil
}

// rewriteNested applies fn to e's value when it is of type typ (a document or
// an array), and returns the element rebuilt around the result.
func rewriteNested(e bson.RawElement, typ byte, fn func(bson.Raw) (bson.Raw, bool, error)) ([]byte, bool, error) {
	val := e.Value()
	if byte(val.Type) != typ {
		return nil, false, nil
	}

	inner, changed, err := fn(bson.Raw(val.Value))
	if err != nil || !changed {
		return nil, false, err
	}

	out := make([]byte, 0, len(e.Key())+len(inner)+2)
	out = append(out, typ)
	out = append(out, e.Key()...)
	out = append(out, 0)
	out = append(out, inner...)

	return out, true, nil
}

// rewriteElements rebuilds doc (a document or an array) with every element fn
// replaces, and reports whether anything changed. Untouched elements are
// copied byte-identical and in order; an unchanged doc is returned as is.
func rewriteElements(doc bson.Raw, fn func(bson.RawElement) ([]byte, bool, error)) (bson.Raw, bool, error) {
	elements, err := doc.Elements()
	if err != nil {
		return doc, false, fmt.Errorf("mongodb: read document elements: %w", err)
	}

	out := make([]byte, 4, len(doc)+16)
	changed := false

	for _, e := range elements {
		next, ok, err := fn(e)
		if err != nil {
			return doc, false, err
		}

		if ok {
			out = append(out, next...)
			changed = true

			continue
		}

		out = append(out, e...)
	}

	if !changed {
		return doc, false, nil
	}

	out = append(out, 0)
	binary.LittleEndian.PutUint32(out[0:4], uint32(len(out)))

	return out, true, nil
}
