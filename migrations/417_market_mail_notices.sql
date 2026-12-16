-- 417_market_mail_notices.sql: a broker's, exchange's, registrar's or fund house's own mail is a
-- notice about money the bank moves, never a payment (Kairav 2026-12-16: "why not match these with the
-- bank txns and add as context? we may miss something if we ignore right?"). Its reading is kept here,
-- matched to the bank's payment of the same amount (evidence 'broker_mail', a "Broker says" line on
-- the payment's page), and asked about (notice_unmatched) when no bank line comes in 10 days.
-- Payments read from such mail before this are set aside by the funds job and become notices there.
BEGIN;

CREATE TABLE IF NOT EXISTS money_notice (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  amount_paise  BIGINT NOT NULL CHECK (amount_paise > 0),
  direction     TEXT NOT NULL CHECK (direction IN ('debit','credit')),
  notice_on     DATE NOT NULL,
  kind          TEXT NOT NULL CHECK (kind IN ('sip','ipo','withdrawal','pay_in','other')),
  broker        TEXT NOT NULL,              -- the sender's name ("Njindiaonline", "Groww")
  about         TEXT,                       -- what the reading named: a fund, a company
  status        TEXT NOT NULL DEFAULT 'waiting' CHECK (status IN ('waiting','linked','unmatched')),
  proposal_id   BIGINT REFERENCES txn_proposal(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS money_notice_open_idx ON money_notice (household_id) WHERE status IN ('waiting','unmatched');
CREATE INDEX IF NOT EXISTS money_notice_proposal_idx ON money_notice (proposal_id) WHERE proposal_id IS NOT NULL;

ALTER TABLE money_notice ENABLE ROW LEVEL SECURITY;
CREATE POLICY money_notice_own ON money_notice FOR SELECT
  USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON money_notice TO money_app;

ALTER TABLE proposal_evidence DROP CONSTRAINT IF EXISTS proposal_evidence_kind_check;
ALTER TABLE proposal_evidence ADD CONSTRAINT proposal_evidence_kind_check
  CHECK (kind IN ('investment_confirmation','refund_notice','other','repeat','order','invoice','broker_mail'));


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
  kinds := kinds || ARRAY['notice_unmatched'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
