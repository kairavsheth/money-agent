-- 420_card_audit_cleanup.sql: closes the open cards the 2026-12-16 audit found to be wrong (Kairav:
-- "i don't want any errenous cards open after this check"). The code fixes in the same PR stop new
-- ones; this takes down the ones already up and undoes the bad records behind them.

BEGIN;

-- Refunds that were never owed or have already come back.
--   Received: card reversals HDFC mailed (Adani ₹2 x3, Nook and Kettle ₹728, Flipkart ₹450,
--   HDFCBPINSU ₹32,884), SmartBuy ₹3,516 (EMT credit 29 Nov), Urban Company ₹993 (credit 6 Dec).
UPDATE obligation SET status = 'closed', closed_at = now(),
    escalation = escalation || '{"closed_by":"audit-2026-12-16","why":"credit already in the books"}'::jsonb
  WHERE household_id = 1 AND kind = 'refund' AND id IN (110, 111, 112, 76, 267, 342, 31, 40)
    AND status IN ('open', 'escalated');
--   Never owed: "Update Awaited" airline mail, HDFC ₹899 (same refund as Rezoni's), Swiggy's
--   "if debited" notice, Tivoli (no debit left), ₹1 (too small to chase).
UPDATE obligation SET status = 'cancelled', closed_at = now(),
    escalation = escalation || '{"closed_by":"audit-2026-12-16","why":"not a refund owed"}'::jsonb
  WHERE household_id = 1 AND kind = 'refund' AND id IN (59, 39, 22, 145, 3)
    AND status IN ('open', 'escalated');

-- "Subscriptions" that aren't: SI money transfer, BEST autopay that was disabled, FASTag top-up
-- ("CARDS Date"), and an NJ SIP.
UPDATE obligation SET status = 'cancelled', closed_at = now(),
    escalation = escalation || '{"closed_by":"audit-2026-12-16","why":"not a subscription"}'::jsonb
  WHERE household_id = 1 AND kind = 'subscription' AND id IN (34, 35, 38, 1970)
    AND status IN ('open', 'escalated');

-- Card accounts made from a bank account's number (HDFC 9253, 9260, 1492 are bank accounts):
-- archive them and move their waiting payments to the bank account.
UPDATE txn_proposal SET registry_id = 5 WHERE id = 2743 AND registry_id = 38 AND entry_id IS NULL;
UPDATE txn_proposal SET registry_id = 4 WHERE id = 2571 AND registry_id = 35 AND entry_id IS NULL;
UPDATE txn_proposal SET registry_id = 1 WHERE id IN (2685, 2687) AND registry_id = 37 AND entry_id IS NULL;
UPDATE account_registry r SET archived_at = now()
  WHERE r.household_id = 1 AND r.id IN (35, 37, 38) AND r.archived_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM posting p WHERE p.account_id = r.account_id)
    AND NOT EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.registry_id = r.id);

-- Depository CAS: the transaction part was read as holdings (quantities summed), so every
-- holdings check was off. Drop those readings and read the files again with the fixed reader.
-- (The importer now keys its readings 'depository-cas-v2:', so the old raw events stay as they are.)
DELETE FROM holding_assertion h USING raw_event r
  WHERE h.raw_event_id = r.id AND r.source_ref LIKE 'depository-cas:%';
UPDATE email_attachment SET status = 'pending', attempts = 0, last_attempt_at = NULL
  WHERE detail->>'document' = 'depository_cas' AND status = 'imported';
UPDATE email_attachment SET status = 'pending', attempts = 0, last_attempt_at = NULL
  WHERE file_name ~* '_(TXN|HLD)\.pdf$' AND status = 'unmatched';

-- NSE weekly balance files (<client>_13605.pdf) now find the NJ funds account: read them again.
UPDATE email_attachment SET status = 'pending', attempts = 0, last_attempt_at = NULL
  WHERE file_name ~* '^[A-Z0-9]+_13605\.pdf$' AND status = 'unmatched';

-- An Axio expense report (CSV) is not a statement.
UPDATE email_attachment SET status = 'ignored', detail = detail || '{"reason":"an expense report, not a statement"}'::jsonb
  WHERE file_name ILIKE 'axio_expense_report%' AND status = 'unmatched';

-- Cards. Whole kinds that were wrong; the jobs reopen any that are still true under the fixed code
-- (holdings after the reread, missed subscriptions, Splitwise items with the new matching).
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE household_id = 1 AND status = 'open'
    AND kind IN ('holdings_mismatch', 'subscription_alert', 'splitwise_unmatched', 'forecast_short', 'digest');

-- Statement cards whose file has moved on (now pending, unmatched, unreadable or ignored).
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
  FROM email_attachment a
  WHERE i.status = 'open' AND i.kind IN ('statement_locked', 'statement_unmatched', 'statement_unreadable')
    AND a.id = (i.payload->>'attachment_id')::bigint AND a.household_id = i.household_id
    AND a.status <> CASE i.kind WHEN 'statement_locked' THEN 'locked' WHEN 'statement_unmatched' THEN 'unmatched'
                                ELSE 'unreadable' END;

-- One "couldn't open" card per member and sender: a password typed into it opens the rest.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
  WHERE i.status = 'open' AND i.kind = 'statement_locked'
    AND EXISTS (SELECT 1 FROM inbox_item n WHERE n.household_id = i.household_id AND n.status = 'open'
                  AND n.kind = 'statement_locked' AND n.member_id IS NOT DISTINCT FROM i.member_id
                  AND lower(n.payload->>'from') = lower(i.payload->>'from') AND n.id > i.id);

-- Single cards found wrong one by one:
--   agent notes with nothing new, old news, or repeats of open cards; the agent's SIP-as-subscription
--   and dead-subscription questions; Tivoli; a second electricity / Airtel card (already paid / asked);
--   duplicate electricity bill cards; Nook and Kettle's reversal read as a loan; the concierge mail;
--   card registry prompts for bank numbers and NJ client codes; the settle-up built from the fake card;
--   two Paras "sold more than bought" cards the buys on record already cover.
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE household_id = 1 AND status = 'open' AND id IN (
    1919, 2539, 2541, 2542, 2544,
    573, 1652, 2540, 2543, 5608,
    1323, 1325,
    1477, 1169,
    4125, 2903, 3480, 2816, 3479,
    1877,
    5683, 5690,
    515, 542, 572, 2981);

-- Cards that point at an obligation this cleanup closed.
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
  FROM obligation o
  WHERE i.status = 'open' AND o.household_id = i.household_id
    AND o.id = COALESCE((i.payload->'flag'->>'obligation_id')::bigint, (i.payload->>'obligation_id')::bigint)
    AND o.status NOT IN ('open', 'escalated');

COMMIT;
