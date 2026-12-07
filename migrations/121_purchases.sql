-- 121_purchases.sql: what was bought, from order, shipping, delivery and invoice emails (package C3).
-- (Numbered after 120, whose order_email it extends, not in C3's 097–099.)
--
-- Package orders reads every order_email once more (purchase_read) for what it says about the order:
-- placed, shipped, delivered or cancelled, the expected delivery date, the return window and the
-- warranty. Emails with the same merchant and order reference are one purchase, linked to the payment
-- its total matched (order_email.proposal_id). Cards: the return window closing, a warranty ending, and
-- an order paid for that never arrived (agent.ReviewPurchases). verdict is what the member said.

BEGIN;

CREATE TABLE purchase (
  id              BIGSERIAL PRIMARY KEY,
  household_id    BIGINT NOT NULL REFERENCES household(id),
  member_id       BIGINT REFERENCES member(id),            -- whose mailbox the order mail reached
  merchant        TEXT NOT NULL,
  order_ref       TEXT NOT NULL,                           -- the order number, or 'pay:<proposal id>'
  item            TEXT,                                    -- from a subject line ("Your order of Boat Rockerz ...")
  proposal_id     BIGINT REFERENCES txn_proposal(id),      -- the payment
  amount_paise    BIGINT CHECK (amount_paise > 0),
  ordered_on      DATE NOT NULL,
  expected_by     DATE,
  shipped_on      DATE,
  delivered_on    DATE,
  cancelled_on    DATE,
  return_days     INT CHECK (return_days BETWEEN 1 AND 365),
  return_by       DATE,                                    -- as written; else delivered_on + return_days
  warranty_months INT CHECK (warranty_months BETWEEN 1 AND 240),
  warranty_until  DATE,                                    -- as written; else (delivered_on or ordered_on) + months
  verdict         TEXT CHECK (verdict IN ('kept','returning','arrived','not_arrived','dismissed')),
  verdict_at      TIMESTAMPTZ,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, merchant, order_ref)
);
CREATE INDEX purchase_proposal_idx ON purchase (proposal_id) WHERE proposal_id IS NOT NULL;

ALTER TABLE order_email
  ADD COLUMN purchase_read BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN event TEXT CHECK (event IN ('ordered','shipped','delivered','cancelled','invoice')),
  ADD COLUMN purchase_id BIGINT REFERENCES purchase(id);
CREATE INDEX order_email_purchase_unread_idx ON order_email (household_id) WHERE NOT purchase_read;

-- Visible to the mailbox's member, and to whoever can see the payment it is linked to.
ALTER TABLE purchase ENABLE ROW LEVEL SECURITY;
CREATE POLICY purchase_visible ON purchase FOR SELECT USING (household_id = app_household() AND (
  member_id = app_member()
  OR (proposal_id IS NOT NULL AND EXISTS (SELECT 1 FROM txn_proposal p WHERE p.id = proposal_id))));
GRANT SELECT ON purchase TO money_app;

COMMIT;
