-- 430_debit_cards.sql: debit cards (Kairav 2026-12-16: "debit card may be associated to multiple
-- accounts and any charge/withdrawal may be from a different account. debit card will have its own
-- card number").
--
-- A debit card is a registry row of kind 'debit_card' with its own number (last4). It holds no money
-- of its own: its ledger account (Assets:DebitCard:<bank>-<last4>) only holds a payment
-- until we know which linked bank account it came from. debit_card_link says which bank accounts a
-- card draws on. A spend is booked to the account the message names, else the card's only linked
-- account, else held on the card until the bank's own alert or statement line settles it.
-- txn_proposal.card_registry_id remembers the debit card a payment was made with.
--
-- Before this, the phone and mail readers called a debit card just "card", so its number was
-- registered as a credit card (Liabilities:Card:...). capture.DebitCards converts those.

BEGIN;

ALTER TABLE account_registry DROP CONSTRAINT IF EXISTS account_registry_kind_check;
ALTER TABLE account_registry ADD CONSTRAINT account_registry_kind_check
  CHECK (kind IN ('bank','card','debit_card','upi','wallet','demat','cash','loan','other'));

CREATE TABLE debit_card_link (
  household_id      BIGINT NOT NULL REFERENCES household(id),
  card_registry_id  BIGINT NOT NULL REFERENCES account_registry(id),
  bank_registry_id  BIGINT NOT NULL REFERENCES account_registry(id),
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (card_registry_id, bank_registry_id)
);
CREATE INDEX debit_card_link_bank_idx ON debit_card_link (bank_registry_id);
ALTER TABLE debit_card_link ENABLE ROW LEVEL SECURITY;
CREATE POLICY debit_card_link_household ON debit_card_link USING (household_id = app_household());
GRANT SELECT, INSERT ON debit_card_link TO money_app;

ALTER TABLE txn_proposal ADD COLUMN card_registry_id BIGINT REFERENCES account_registry(id);
ALTER TABLE txn_proposal DROP CONSTRAINT IF EXISTS txn_proposal_account_kind_check;
ALTER TABLE txn_proposal ADD CONSTRAINT txn_proposal_account_kind_check
  CHECK (account_kind IN ('bank','card','debit_card','upi','wallet'));

-- Inbox kind: "which account did this debit card payment come from?", asked when no proof came.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  IF def IS NULL THEN
    RETURN;
  END IF;
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_0-9]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['debit_card_paid_from'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
