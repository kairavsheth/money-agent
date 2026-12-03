-- 007_obligations_engine.sql: P4 obligations engine (backend/oblig).
--  * a card statement's payment due date, minimum due and total due, kept with the import so a card
--    bill obligation can be opened from it (by the system, after the member's import commits)
--  * one ledger entry closes at most one obligation
--  * the inbox kinds obligations escalate to

BEGIN;

ALTER TABLE statement_import
  ADD COLUMN due_date          DATE,
  ADD COLUMN minimum_due_paise BIGINT CHECK (minimum_due_paise >= 0),
  ADD COLUMN total_due_paise   BIGINT CHECK (total_due_paise >= 0);

CREATE UNIQUE INDEX obligation_match_entry_idx ON obligation_match (entry_id) WHERE entry_id IS NOT NULL;
CREATE INDEX obligation_match_obligation_idx ON obligation_match (obligation_id);

-- Inbox kinds: a card bill coming due (5 and 1 days before, overdue, only the minimum paid); a
-- subscription's missed charge or price change; a refund past its due date (with a drafted follow-up);
-- a reimbursement to chase (weekly).
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  -- The constraint may read kind IN (...), ARRAY['a'::text, ...] or '{a,b}'::text[]: take every word
  -- that isn't SQL.
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['card_bill_due','subscription_alert','refund_overdue','reimbursement_followup'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  -- Written back as a quoted IN list, the form every other migration can read.
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
