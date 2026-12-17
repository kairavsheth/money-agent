-- 460_statement_reconcile.sql: statement readings that didn't add up are taken back, so they can be
-- read again properly.
--
-- Kairav (2026-12-16): no erroneous cards, and none of the sort should come back. The nightly books
-- check's "missing payment" cards were mostly not missing payments:
--   - Four HDFC statements (9270 for March, April and May; 9253 for March) were imported from a text
--     layer whose figures didn't add up (36 rows skipped in April: every SWEEP-IN CREDIT), because
--     docling's reading didn't add up either and the importer kept the text layer's. Their daily
--     balances then said money was missing on most days. The intake now never imports such a
--     reading: the backfill processor reads the file instead (ingest/email askReader).
--   - Statement lines and alerts of one payment weren't matched when the alert came from another
--     member's phone (row-level security let the import change only its own member's captures),
--     so NJ debits were booked twice. capture.ReconcileStatements now matches them as the system.
--   - Accounts whose alerts were in the books before their first statement never got an opening
--     balance. ingest.SyncOpenings keeps it.
--
-- statement_void lists raw events of a reading taken back. ingest.ReverseVoided (people tick)
-- reverses whatever they posted; a new reading of the file reuses them (raw events are immutable
-- and keyed on the line, so the same line comes back on the same event).

BEGIN;

CREATE TABLE statement_void (
  raw_event_id BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id BIGINT NOT NULL REFERENCES household(id),
  why          TEXT NOT NULL,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE statement_void ENABLE ROW LEVEL SECURITY;
CREATE POLICY statement_void_household ON statement_void USING (household_id = app_household());
GRANT SELECT, DELETE ON statement_void TO money_app;

-- The four readings (statement_import 59, 62, 63, 64 in prod household 1): the file event and every
-- line event of the same import (one import writes them all with one received_at).
CREATE TEMP TABLE bad_import ON COMMIT DROP AS
SELECT i.id, i.household_id, i.registry_id, i.raw_event_id AS file_event, r.received_at
FROM statement_import i JOIN raw_event r ON r.id = i.raw_event_id
WHERE i.household_id = 1 AND i.id IN (59, 62, 63, 64);

INSERT INTO statement_void (raw_event_id, household_id, why)
SELECT b.file_event, b.household_id, 'statement ' || b.id || ': figures did not add up' FROM bad_import b
UNION ALL
SELECT r.id, b.household_id, 'statement ' || b.id || ': figures did not add up'
FROM bad_import b JOIN raw_event r ON r.household_id = b.household_id AND r.source = 'csv'
  AND r.source_ref LIKE 'stmt:' || b.registry_id || ':%' AND r.received_at = b.received_at
ON CONFLICT DO NOTHING;

-- Their balances go (the new reading asserts its own), and the files are read again.
ALTER TABLE balance_assertion DISABLE TRIGGER balance_assertion_immutable;
DELETE FROM balance_assertion a USING bad_import b WHERE a.raw_event_id = b.file_event;
ALTER TABLE balance_assertion ENABLE TRIGGER balance_assertion_immutable;

UPDATE email_attachment a SET status = 'pending', statement_import_id = NULL, attempts = 0, last_attempt_at = NULL,
    detail = '{"reason": "read again: the first reading did not add up"}'::jsonb
  FROM bad_import b WHERE a.statement_import_id = b.id;

DELETE FROM statement_import i USING bad_import b WHERE i.id = b.id;

COMMIT;
