DROP INDEX IF EXISTS queries_dynamic_sql_idx;

--bun:split

ALTER TABLE queries
    DROP CONSTRAINT IF EXISTS queries_dynamic_sql_check;

--bun:split

ALTER TABLE queries
    DROP COLUMN IF EXISTS dynamic_sql;
