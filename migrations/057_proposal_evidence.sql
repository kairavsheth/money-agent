-- 057_proposal_evidence.sql: messages that back up a payment without being one.
--
-- "Your SIP of Rs 5000 has been processed" (a fund distributor) or a merchant's "refund initiated"
-- is not a transaction: the bank reports the money itself. Kept as evidence on the payment it is
-- about, so the card and the entry can show it (Kairav, 2026-12-07). Refund notices also open a
-- refund obligation (oblig.FromMessage), which the credit later closes.

BEGIN;

CREATE TABLE proposal_evidence (
  proposal_id   BIGINT NOT NULL REFERENCES txn_proposal(id),
  raw_event_id  BIGINT NOT NULL REFERENCES raw_event(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  kind          TEXT NOT NULL CHECK (kind IN ('investment_confirmation','refund_notice','other')),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (proposal_id, raw_event_id)
);
CREATE INDEX proposal_evidence_raw_idx ON proposal_evidence (raw_event_id);

ALTER TABLE proposal_evidence ENABLE ROW LEVEL SECURITY;
-- Visible with the proposal it backs (txn_proposal's own policy decides who sees that).
CREATE POLICY proposal_evidence_household ON proposal_evidence FOR SELECT
  USING (household_id = app_household() AND EXISTS (SELECT 1 FROM txn_proposal p WHERE p.id = proposal_id));
GRANT SELECT ON proposal_evidence TO money_app;

COMMIT;
