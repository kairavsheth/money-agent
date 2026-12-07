-- 120_order_email.sql: order, invoice, booking and bill emails read for the payment they name.
--
-- Every 'other' email (not an alert or a statement) is read once by package orders: the total it
-- charged, the merchant (from the sender) and the order reference. One with a total is matched to a
-- debit of the same amount in the household, whoever's phone reported it, within days of the email:
-- the email becomes 'order' evidence on that payment, which shares it with the mailbox's member when
-- they are not the payer (119's trigger). Unmatched ones are tried again for ten days.

BEGIN;

CREATE TABLE order_email (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT REFERENCES member(id),          -- whose mailbox it reached
  merchant      TEXT,
  order_ref     TEXT,
  amount_paise  BIGINT CHECK (amount_paise > 0),
  sent_at       TIMESTAMPTZ NOT NULL,
  status        TEXT NOT NULL CHECK (status IN ('none','unmatched','ambiguous','matched')),
  proposal_id   BIGINT REFERENCES txn_proposal(id),
  checked_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK ((status = 'matched') = (proposal_id IS NOT NULL))
);
CREATE INDEX order_email_open_idx ON order_email (household_id, sent_at) WHERE status IN ('unmatched','ambiguous');
CREATE INDEX order_email_proposal_idx ON order_email (proposal_id) WHERE proposal_id IS NOT NULL;

ALTER TABLE order_email ENABLE ROW LEVEL SECURITY;
CREATE POLICY order_email_visible ON order_email FOR SELECT USING (household_id = app_household() AND (
  member_id = app_member()
  OR (proposal_id IS NOT NULL AND EXISTS (SELECT 1 FROM txn_proposal p WHERE p.id = proposal_id))));
GRANT SELECT ON order_email TO money_app;

COMMIT;
