-- 1. HDFC account statements read the "Customer ID" printed above "Account Number" as the account
-- (so "no account ends in 5113"), and a Markdown summary table's |---| rule hid the closing balance
-- that sends a statement to the bank account when a card shares its last four digits. Both are
-- fixed; statements left unmatched for either go back to pending. One that still has no account
-- fails again with the same card.
UPDATE email_attachment SET status = 'pending', last_attempt_at = NULL,
  detail = jsonb_build_object('reason', 'retrying: account number read again', 'retried_after', detail->>'reason')
WHERE status = 'unmatched'
  AND (detail->>'reason' LIKE 'no account you can see in the registry ends in %'
    OR (detail->>'reason' LIKE '%more than one account ends in %'
        AND detail->'candidates' @> '[{"kind": "card"}]' AND detail->'candidates' @> '[{"kind": "bank"}]'));

-- 2. Add-on cards: their lines are printed on the primary card's statement, and earlier readings
-- dropped the holder column, so they were posted with no spender while the add-on holder's own
-- phone captures (on their own card) stayed pending. A statement line with no capture of its own
-- that matches a pending capture on another member's card of the same bank (same amount, debit,
-- within three days) is that member's add-on spend: attribute it to them, and let the capture's
-- answer categorise the statement's entry instead of posting it twice. Spender answers stay.
CREATE TEMP TABLE addon_fix ON COMMIT DROP AS
WITH lines AS (
  SELECT e.id AS entry_id, e.household_id, e.entry_date, src.id AS reg, src.legal_owner_member_id AS owner, src.institution, abs(po.amount_paise) AS paise
  FROM journal_entry e
  JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv'
  JOIN posting po ON po.entry_id = e.id AND po.amount_paise < 0
  JOIN account_registry src ON src.account_id = po.account_id AND src.kind = 'card'
  WHERE NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
    AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
), pick AS (
  SELECT DISTINCT ON (p.id) p.id AS proposal_id, l.entry_id, ar.legal_owner_member_id AS holder, l.reg, l.paise, l.entry_date
  FROM lines l
  JOIN account_registry ar ON ar.household_id = l.household_id AND ar.kind = 'card' AND ar.institution = l.institution
    AND ar.legal_owner_member_id <> l.owner
  JOIN txn_proposal p ON p.registry_id = ar.id AND p.status = 'pending' AND p.entry_id IS NULL AND p.direction = 'debit'
    AND p.amount_paise = l.paise AND p.occurred_on BETWEEN l.entry_date - 3 AND l.entry_date + 3
  ORDER BY p.id, abs(p.occurred_on - l.entry_date), l.entry_id
)
SELECT DISTINCT ON (entry_id) entry_id, proposal_id, holder, reg FROM pick ORDER BY entry_id, proposal_id
;

INSERT INTO txn_attribution (entry_id, household_id, paid_from_registry_id, spent_by_member_id, inferred)
SELECT f.entry_id, e.household_id, f.reg, f.holder, '{"spent_by": "addon_holder"}'::jsonb
FROM addon_fix f JOIN journal_entry e ON e.id = f.entry_id
ON CONFLICT (entry_id) DO UPDATE SET spent_by_member_id = EXCLUDED.spent_by_member_id,
  paid_from_registry_id = EXCLUDED.paid_from_registry_id,
  inferred = txn_attribution.inferred || EXCLUDED.inferred
WHERE txn_attribution.answered_at IS NULL;

UPDATE txn_proposal p SET entry_id = f.entry_id
FROM addon_fix f
WHERE p.id = f.proposal_id AND p.entry_id IS NULL
  AND EXISTS (SELECT 1 FROM txn_attribution a WHERE a.entry_id = f.entry_id AND a.spent_by_member_id = f.holder);
