-- 421_card_audit_followup.sql: after 420 ran (2026-12-16), a second look at prod's open cards.

BEGIN;

-- The electricity bill's "Who pays it?" is a real question (the household bill has no payer yet).
-- Keep one card: the BEST notice. The Bajaj Pay reminder for the same bill steps aside.
UPDATE found_notice SET status = 'stale', decided_at = now()
  WHERE household_id = 1 AND id = 78 AND status = 'asked';
UPDATE inbox_item SET status = 'open', resolved_at = NULL
  WHERE household_id = 1 AND id = 1323 AND status = 'resolved' AND kind = 'bill_found'
    AND EXISTS (SELECT 1 FROM found_notice WHERE id = 76 AND status = 'asked');

-- Agent notes posted before 420 deployed that repeat the open bill cards, or name a refund and
-- subscriptions 420 closed.
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE household_id = 1 AND status = 'open' AND id IN (11343, 11345, 11346, 11376, 11377);

-- Not subscriptions: an NJ SIP, and the Google Play mandate notice read as "HDFC Bank! There".
UPDATE obligation SET status = 'cancelled', closed_at = now(),
    escalation = escalation || '{"closed_by":"audit-2026-12-16","why":"not a subscription"}'::jsonb
  WHERE household_id = 1 AND kind = 'subscription' AND id IN (1971, 328) AND status IN ('open', 'escalated');

-- A CAS row read a price as the JIO share count (1431.2 shares on 31 Oct); the reader now refuses
-- fractional share counts.
DELETE FROM holding_assertion WHERE household_id = 1 AND id = 701 AND qty = 1431.2;
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE household_id = 1 AND status = 'open' AND id = 11406;

COMMIT;
