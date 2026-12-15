-- Emailed attachments given up on only because docling was cold or slow (503/504, or a timeout) go
-- back to pending: /tick now retries those instead of marking them unreadable or ignored for good.
-- Their "Couldn't read" cards are closed; a real failure on the retry opens a new one.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
FROM email_attachment a
WHERE i.household_id = a.household_id AND i.status = 'open' AND i.dedupe_key = 'email_att:' || a.id || ':unreadable'
  AND a.status IN ('unreadable', 'ignored')
  AND a.detail->>'reason' ~ 'docling: (50[234] |.*(Timeout|deadline exceeded))';

UPDATE email_attachment SET status = 'pending', attempts = 1,
  detail = jsonb_build_object('reason', 'waiting for docling', 'retried_after', detail->>'reason')
WHERE status IN ('unreadable', 'ignored')
  AND detail->>'reason' ~ 'docling: (50[234] |.*(Timeout|deadline exceeded))';
