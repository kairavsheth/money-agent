-- Card statements left unmatched only because a bank account ends in the same four digits (a UPI
-- RuPay credit card's number often ends like the linked savings account) go back to pending: the
-- matcher now sends a statement with dues to the card. Their "Which account?" cards are closed.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
FROM email_attachment a
WHERE i.household_id = a.household_id AND i.status = 'open' AND i.dedupe_key = 'email_att:' || a.id || ':unmatched'
  AND a.status = 'unmatched' AND a.detail->>'reason' LIKE 'more than one account ends in %'
  AND a.detail->'candidates' @> '[{"kind": "card"}]' AND a.detail->'candidates' @> '[{"kind": "bank"}]';

UPDATE email_attachment SET status = 'pending', last_attempt_at = NULL,
  detail = jsonb_build_object('reason', 'retrying: a card and a bank account end alike', 'retried_after', detail->>'reason')
WHERE status = 'unmatched' AND detail->>'reason' LIKE 'more than one account ends in %'
  AND detail->'candidates' @> '[{"kind": "card"}]' AND detail->'candidates' @> '[{"kind": "bank"}]';
