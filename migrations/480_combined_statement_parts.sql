-- 480_combined_statement_parts.sql: Nitin's combined HDFC statements (savings 9253 + 6222 in one
-- file) read from the text layer kept only the first account.
--
-- Kairav (2026-12-16): no erroneous cards. After the old cards were taken down, the books check
-- opened one card: HDFC-6222 "₹2,908 missing between 1 Apr and 1 Jul". Nothing was missing: the
-- April and May statements (and August to November) hold a 6222 section, but the text-layer reader
-- read the file as one account, found 9253's table and dropped the rest. Only docling's readings
-- (March, June, July) split the file per account. statement.Read now counts the accounts a file
-- names and refuses a reading that leaves any out (statement.Check), so the file is read per
-- account or goes to docling / the backfill processor.
--
-- The six readings are taken back the way 460 took back its four: their events are voided
-- (ingest.ReverseVoided reverses what they posted, a new reading reuses them), their balances
-- go, and the files are read again.

BEGIN;

CREATE TEMP TABLE bad_import ON COMMIT DROP AS
SELECT i.id, i.household_id, i.registry_id, i.raw_event_id AS file_event, r.received_at
FROM statement_import i JOIN raw_event r ON r.id = i.raw_event_id
JOIN email_attachment a ON a.statement_import_id = i.id
WHERE i.household_id = 1 AND i.id IN (51, 52, 53, 54, 60, 61) AND a.detail->>'source' = 'pdf-text';

INSERT INTO statement_void (raw_event_id, household_id, why)
SELECT b.file_event, b.household_id, 'statement ' || b.id || ': one account of a combined statement read' FROM bad_import b
UNION ALL
SELECT r.id, b.household_id, 'statement ' || b.id || ': one account of a combined statement read'
FROM bad_import b JOIN raw_event r ON r.household_id = b.household_id AND r.source = 'csv'
  AND r.source_ref LIKE 'stmt:' || b.registry_id || ':%' AND r.received_at = b.received_at
ON CONFLICT DO NOTHING;

ALTER TABLE balance_assertion DISABLE TRIGGER balance_assertion_immutable;
DELETE FROM balance_assertion a USING bad_import b WHERE a.raw_event_id = b.file_event;
ALTER TABLE balance_assertion ENABLE TRIGGER balance_assertion_immutable;

UPDATE email_attachment a SET status = 'pending', statement_import_id = NULL, attempts = 0, last_attempt_at = NULL,
    detail = '{"reason": "read again: only one account of a combined statement was read"}'::jsonb
  FROM bad_import b WHERE a.statement_import_id = b.id;

DELETE FROM statement_import i USING bad_import b WHERE i.id = b.id;

-- The card it opened goes; the books check opens it again only if the new readings leave a gap.
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE household_id = 1 AND kind = 'missing_transaction' AND status = 'open' AND dedupe_key LIKE 'gap:392:%';

COMMIT;
