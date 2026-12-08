-- 140_card_payments.sql: credit card bill payments are transfers, never income.
--
-- Kairav (2026-12-08): a payment into a credit card ("PAYMENT OF Rs. 6942.00 RECEIVED TOWARDS YOUR
-- CREDIT CARD", and the same payment again a day later as "was credited to your card") was filed as
-- money in. It is money moved from one of the household's bank accounts, and that bank's debit SMS
-- often never comes: the bank side may only arrive with the next emailed statement. The paying
-- account is set only when that debit (SMS or statement line) is matched, never guessed.
--
-- card_payment records each payment into a card that was filed as a transfer (backend/cardpay): the
-- card side sits in the transfer clearing account until settle.PairTransfers finds the bank's debit
-- and books the pair (household_transfer).
--   proposal_id: the captured SMS/email behind it; entry_id: a statement line posted for it;
--   reclass_entry_id: the entry that moved an earlier booking (income) to the clearing account.

BEGIN;

CREATE TABLE card_payment (
  id               BIGSERIAL PRIMARY KEY,
  household_id     BIGINT NOT NULL REFERENCES household(id),
  card_registry_id BIGINT NOT NULL REFERENCES account_registry(id),
  proposal_id      BIGINT UNIQUE REFERENCES txn_proposal(id),
  entry_id         BIGINT UNIQUE REFERENCES journal_entry(id),
  reclass_entry_id BIGINT REFERENCES journal_entry(id),
  amount_paise     BIGINT NOT NULL CHECK (amount_paise > 0),
  paid_on          DATE NOT NULL,
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (proposal_id IS NOT NULL OR entry_id IS NOT NULL)
);
CREATE INDEX card_payment_card_idx ON card_payment (household_id, card_registry_id, paid_on);

ALTER TABLE card_payment ENABLE ROW LEVEL SECURITY;
CREATE POLICY card_payment_read ON card_payment FOR SELECT
  USING (household_id = app_household() AND can_see_registry(card_registry_id));
GRANT SELECT ON card_payment TO money_app;

COMMIT;
