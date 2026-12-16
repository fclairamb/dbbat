-- Marks a statement that carries dynamic SQL dbbat could not read: a payload
-- built at run time (`EXEC(@v)`, `EXECUTE IMMEDIATE v_stmt`,
-- `PREPARE s FROM @v`). NULL is "not flagged", which is not the same as "no
-- dynamic SQL": every row written before this migration is NULL, and so is every
-- PostgreSQL and MongoDB statement. The value is sealed by the query chain
-- whenever it is set (see queryChainPayload), so no backfill: rewriting a sealed
-- row is exactly what the chain forbids.
ALTER TABLE queries ADD COLUMN dynamic_sql text;

--bun:split

ALTER TABLE queries ADD CONSTRAINT queries_dynamic_sql_check
    CHECK (dynamic_sql IS NULL OR dynamic_sql IN ('opaque'));

--bun:split

-- Partial index on uid: the marked set is small relative to the queries table,
-- and the listing paginates on uid.
CREATE INDEX queries_dynamic_sql_idx ON queries (uid) WHERE dynamic_sql IS NOT NULL;
