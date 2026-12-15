-- Emailed PDFs that aren't statements, contract notes or a CAS (Kairav 2026-12-15: "start developing
-- parsers and ingestion for those as well; an invoice from amazon should be read and context should
-- be added to txn"). Package docread names each file (rules, else a cheap model on the redacted first
-- page) and reads the kinds that feed something (code first, else Claude Haiku with literal checks):
--   invoice / receipt / ticket  seller, invoice no., items, how paid: evidence and context on the payment
--   broker_ledger / balance_report  the closing funds balance: checks the broker funds account
--   trades                      the exchange's trades: checked against contract notes (trades_unconfirmed)
--   dividend                    the dividend tracker (invtrack, read in code)
--   policy / fd_advice / utility_bill  renewal and maturity deadlines, bills (found)
--   tds_certificate / tax_notice  kept for the CA
-- Everything else is named and kept. The attachment's status becomes 'read'.
BEGIN;

CREATE TABLE IF NOT EXISTS pdf_document (
  attachment_id   BIGINT PRIMARY KEY REFERENCES email_attachment(id),
  household_id    BIGINT NOT NULL REFERENCES household(id),
  member_id       BIGINT NOT NULL REFERENCES member(id),
  raw_event_id    BIGINT NOT NULL REFERENCES raw_event(id),
  kind            TEXT NOT NULL,
  classified_by   TEXT NOT NULL CHECK (classified_by IN ('rules','model','processor')),
  read_by         TEXT,                     -- 'code', the model's id, 'processor'; NULL: not read
  facts           JSONB,                    -- docread.Purchase, Funds, TradeList, PolicyDoc, TaxDoc
  status          TEXT NOT NULL CHECK (status IN (
                    'kept',        -- named; nothing to read for this kind
                    'read',        -- read; used where it goes (dividend, deadline, CA papers)
                    'unmatched',   -- a purchase with no payment found yet (retried for 10 days)
                    'ambiguous',   -- a purchase several payments could be
                    'matched',     -- a purchase linked to proposal_id
                    'checked',     -- a funds balance or trade list checked against the books
                    'failed')),    -- couldn't be read (note says why)
  doc_date        DATE,
  total_paise     BIGINT,
  proposal_id     BIGINT REFERENCES txn_proposal(id),
  note            TEXT,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS pdf_document_open_idx ON pdf_document (household_id, kind)
  WHERE status IN ('unmatched','ambiguous','read');
CREATE INDEX IF NOT EXISTS pdf_document_proposal_idx ON pdf_document (proposal_id) WHERE proposal_id IS NOT NULL;

ALTER TABLE pdf_document ENABLE ROW LEVEL SECURITY;
-- The mailbox member's, like the attachment; a matched invoice is also seen with its payment, read on
-- the owner role by package sources after the API checks the payment is the member's to see.
CREATE POLICY pdf_document_own ON pdf_document FOR SELECT
  USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON pdf_document TO money_app;

-- 'read': the attachment was read as a document (pdf_document), not imported as a statement.
ALTER TABLE email_attachment DROP CONSTRAINT IF EXISTS email_attachment_status_check;
ALTER TABLE email_attachment ADD CONSTRAINT email_attachment_status_check
  CHECK (status IN ('pending','imported','locked','unmatched','unreadable','ignored','read'));

-- 'invoice': an emailed invoice, receipt or ticket PDF that names the payment.
ALTER TABLE proposal_evidence DROP CONSTRAINT IF EXISTS proposal_evidence_kind_check;
ALTER TABLE proposal_evidence ADD CONSTRAINT proposal_evidence_kind_check
  CHECK (kind IN ('investment_confirmation','refund_notice','other','repeat','order','invoice'));

-- pdf_read: while a backfill run's processing is external, the backfill processor names and reads
-- these files instead of the pdf_classify / pdf_extract models (subject 'email_att:<id>').
ALTER TABLE external_item DROP CONSTRAINT IF EXISTS external_item_kind_check;
ALTER TABLE external_item ADD CONSTRAINT external_item_kind_check
  CHECK (kind IN ('sms_parse','email_triage','s1_decide','pdf_tables','pdf_read'));

-- Inbox kind: trades the exchange confirmed that no contract note has booked after 3 working days.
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
  kinds := kinds || ARRAY['trades_unconfirmed'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

-- Files PR 101 and earlier set aside as not statements are read again as documents on the next tick:
-- the ones given up on for not being a statement, not the ones sent to an unread alias.
UPDATE email_attachment a SET status = 'pending', last_attempt_at = NULL,
  detail = jsonb_build_object('reason', 'waiting to be read as a document', 'was', a.detail->>'reason')
FROM email_message m
WHERE m.raw_event_id = a.raw_event_id
  AND COALESCE(a.detail->>'reason', '') NOT LIKE 'sent to an alias%' AND COALESCE(a.detail->>'reason', '') <> 'not an AIS'
  AND (a.status = 'ignored'
    OR (a.status = 'unreadable' AND (a.detail->>'reason' LIKE 'couldn''t find the closing balance%'
      OR lower(m.header_from) ~ '(nse\.co\.in|nseindia\.com|bseindia\.(in|com)|zerodha\.(net|com)|groww\.in|njindiaonline\.(in|com)|njwealth\.in|kfintech\.com|mufg\.com)>?\s*$')));
-- Their "Couldn't read" cards close; a real failure opens a new one.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
FROM email_attachment a
WHERE i.household_id = a.household_id AND i.status = 'open' AND i.dedupe_key = 'email_att:' || a.id || ':unreadable'
  AND a.status = 'pending' AND a.detail->>'reason' = 'waiting to be read as a document';

COMMIT;
