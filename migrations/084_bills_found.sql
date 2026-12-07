-- 084_bills_found.sql: household bills found from sources (H1).
--
-- A bill can now be tied to the biller that sends it (biller_key, e.g. 'tata_power', plus the last 4
-- digits of the consumer number when the notice shows them) so that each new bill email or SMS
-- updates it: the amount billed and the due date it names (billed_*). source says whether it was
-- added by hand or accepted from a found notice. Water and postpaid mobile bills are new kinds.

BEGIN;

ALTER TABLE household_bill DROP CONSTRAINT household_bill_kind_check;
ALTER TABLE household_bill ADD CONSTRAINT household_bill_kind_check
  CHECK (kind IN ('electricity','gas','broadband','maintenance','rent','school_fees','water','mobile','other'));

ALTER TABLE household_bill
  ADD COLUMN biller_key          TEXT,
  ADD COLUMN account_ref         TEXT NOT NULL DEFAULT '',          -- last 4 of the consumer / account number, '' unknown
  ADD COLUMN source              TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual','found')),
  ADD COLUMN billed_paise        BIGINT CHECK (billed_paise > 0),   -- what the latest notice billed
  ADD COLUMN billed_due_on       DATE,                              -- the due date that notice named
  ADD COLUMN billed_raw_event_id BIGINT REFERENCES raw_event(id);

CREATE UNIQUE INDEX household_bill_biller_idx ON household_bill (household_id, biller_key, account_ref)
  WHERE biller_key IS NOT NULL;

COMMIT;
