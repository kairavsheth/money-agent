-- 006_obligations.sql: P4 obligations (money expected to move later). The table is schema.sql's; this
-- adds a dedupe key so re-reading the same email or SMS never opens a second obligation, and the
-- inbox kinds obligations escalate to.

BEGIN;

ALTER TABLE obligation
  ADD COLUMN dedupe_key  TEXT,
  ADD COLUMN title       TEXT NOT NULL DEFAULT '',
  ADD COLUMN context_id  BIGINT REFERENCES context(id);
CREATE UNIQUE INDEX obligation_dedupe_idx ON obligation (household_id, dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX obligation_open_idx ON obligation (household_id, kind) WHERE status IN ('open','escalated');

COMMIT;
