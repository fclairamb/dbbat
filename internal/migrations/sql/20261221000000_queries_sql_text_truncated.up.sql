-- True when queries.sql_text is only the first bytes of a longer statement (the
-- proxies cap stored text at 8 KB). Approval patterns match the full text, so
-- the flag tells an approver that what they see is a cut. Rows written before
-- this migration are false, which is "not known to be cut".
ALTER TABLE queries ADD COLUMN sql_text_truncated boolean NOT NULL DEFAULT false;

--bun:split
