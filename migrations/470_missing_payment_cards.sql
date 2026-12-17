-- 470_missing_payment_cards.sql: takes down the old "missing payment" cards now, instead of at the
-- next nightly books check (2:30 AM IST).
--
-- Kairav (2026-12-17): "Incorrect missing payment cards are not dismissed yet". The 387 cards came
-- from the old one-card-per-statement-day check. PR 125 changed the check and PR 126 fixed the
-- causes, but the nightly check last ran before either was deployed. Checked against prod on
-- 2026-12-17 05:30 UTC: with the voided statements gone and the openings synced, one gap is left
-- (HDFC-6222, ₹26 of June interest that July's opening already counts), and this PR stops it.
-- Every open card goes; the books check runs at the next tick and opens a card only for a gap that
-- is still there.

BEGIN;

UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE kind = 'missing_transaction' AND status = 'open';

UPDATE job SET next_run_at = now() WHERE kind = 'books_check';

COMMIT;
