-- Contract notes refused only because the printed net sat a few paise from the trades (a price
-- printed to the paisa, times the quantity) go back to pending: the importer now allows for it.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
FROM email_attachment a
WHERE i.household_id = a.household_id AND i.status = 'open' AND i.dedupe_key LIKE 'email_att:' || a.id || ':%'
  AND a.status = 'unreadable' AND a.detail->>'reason' LIKE 'bad investment document: contract note %: the trades and charges come to %';

UPDATE email_attachment SET status = 'pending', last_attempt_at = NULL,
  detail = jsonb_build_object('reason', 'retrying: rounding allowance for printed prices', 'retried_after', detail->>'reason')
WHERE status = 'unreadable' AND detail->>'reason' LIKE 'bad investment document: contract note %: the trades and charges come to %';
