-- Contract notes refused only because the demat account carries its BO ID rather than the broker's
-- client code go back to pending: the note's PAN, when it fits the owner's, now vouches for it.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
FROM email_attachment a
WHERE i.household_id = a.household_id AND i.status = 'open' AND i.dedupe_key LIKE 'email_att:' || a.id || ':%'
  AND a.status = 'unreadable' AND a.detail->>'reason' LIKE 'bad investment document: contract note % is for client code %';

UPDATE email_attachment SET status = 'pending', last_attempt_at = NULL,
  detail = jsonb_build_object('reason', 'retrying: client code checked against the owner''s PAN', 'retried_after', detail->>'reason')
WHERE status = 'unreadable' AND detail->>'reason' LIKE 'bad investment document: contract note % is for client code %';
