-- 490_combined_statement_docling.sql: the re-reads of Nitin's combined statements (migration 480)
-- that docling did.
--
-- docling's readings were checked against the accounts its own Markdown names, which can miss the
-- headers it puts in table cells; three of them (August, October, November) came back as 9253 only,
-- and May's named an RM's phone number as the account (unmatched). statement.Read now also counts
-- the accounts in the PDF's text layer (only those with transactions), so a reading of fewer goes to
-- the backfill processor. The three readings are taken back like 480's, and May is read again.

BEGIN;

CREATE TEMP TABLE bad_import ON COMMIT DROP AS
SELECT i.id, i.household_id, i.registry_id, i.raw_event_id AS file_event, r.received_at
FROM statement_import i JOIN raw_event r ON r.id = i.raw_event_id
JOIN email_attachment a ON a.statement_import_id = i.id
WHERE i.household_id = 1 AND a.id IN (32, 213, 391) AND a.detail->>'source' = 'docling' AND a.detail->>'accounts' IS NULL;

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

UPDATE email_attachment SET status = 'pending', attempts = 0, last_attempt_at = NULL,
    detail = '{"reason": "read again: docling named the wrong account"}'::jsonb
  WHERE household_id = 1 AND id = 636 AND status = 'unmatched';
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE household_id = 1 AND dedupe_key = 'email_att:636:unmatched' AND status = 'open';

COMMIT;
