-- 034_settlement.sql: P5 exit check from documents that arrive by email. Each contract note's net
-- obligation is matched to the bank entry that settled it; a note with no bank entry, or a bank
-- entry to or from a broker with no note, opens an inbox item.

BEGIN;

-- One row per contract note settled by a bank entry. Several notes of one broker and day can share
-- an entry (they settle together).
CREATE TABLE settlement_match (
  contract_note_id  BIGINT PRIMARY KEY REFERENCES contract_note(id),
  household_id      BIGINT NOT NULL REFERENCES household(id),
  entry_id          BIGINT NOT NULL REFERENCES journal_entry(id),
  matched_by        TEXT NOT NULL CHECK (matched_by IN ('auto','member')),
  matched_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX settlement_match_entry_idx ON settlement_match (entry_id);

ALTER TABLE settlement_match ENABLE ROW LEVEL SECURITY;
CREATE POLICY settlement_match_owner ON settlement_match USING (
  EXISTS (SELECT 1 FROM contract_note c WHERE c.id = settlement_match.contract_note_id
          AND c.household_id = app_household() AND c.owner_member_id = app_member()));
GRANT SELECT ON settlement_match TO money_app;

-- Copied from 032: reads both forms the kind constraint is stored in ('{a,b}'::text[] after 020,
-- and the quoted list), so the existing kinds are kept.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  IF def LIKE '%{%' THEN
    kinds := string_to_array(substring(def from '\{([a-z_,]*)\}'), ',');
  ELSE
    SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '''([a-z_]+)''', 'g') AS m;
  END IF;
  kinds := kinds || ARRAY['settlement_unmatched','broker_txn_unmatched'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ', ') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
