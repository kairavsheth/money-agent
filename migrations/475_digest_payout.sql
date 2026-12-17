-- 475_digest_payout.sql: a Groww market digest (2026-12-02) was read as a ₹3,450 payout: the generic
-- reader took the first rupee figure (a share price) because "withdrawal" appeared elsewhere in the
-- mail. brokermail now only reads an amount near a payout word. This takes back that one reading in
-- prod household 1 and its "no such credit" card; nothing was booked from it.
BEGIN;

UPDATE inbox_item SET status = 'resolved', resolved_at = now()
WHERE household_id = 1 AND dedupe_key = 'payout:1' AND status = 'open'
  AND EXISTS (SELECT 1 FROM broker_payout p WHERE p.id = 1 AND p.household_id = 1 AND p.amount_paise = 345000
              AND p.paid_on = '2026-12-02' AND p.broker = 'groww');

DELETE FROM broker_payout p WHERE p.id = 1 AND p.household_id = 1 AND p.amount_paise = 345000
  AND p.paid_on = '2026-12-02' AND p.broker = 'groww'
  AND NOT EXISTS (SELECT 1 FROM broker_transfer t WHERE t.payout_id = p.id);

COMMIT;
