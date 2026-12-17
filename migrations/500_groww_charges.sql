-- 500_groww_charges.sql: Groww's funds ledger (Kairav uploaded it 2026-12-17) showed ₹235.97 of
-- charges missing from the books. Most of it, the DP charges taken on each sell day, is printed on
-- a separate DP charges page of every Groww contract note, which the reader skipped (Kairav: "there
-- is a separate DP charges page on every Groww contract note which has been missed"). The reader now
-- books that page; here every Groww contract note read so far goes back to pending so it is read
-- again (its trades are already in, so only the DP charges are new).
--
-- Two charges are on no contract note and are booked here once, as Kairav chose ("Just book these
-- now"): the DDPI fee (21 Aug, ₹118) and 3 paise of rounding on the 1 Jun settlement. Prod
-- household 1 only; does nothing elsewhere or if already booked.
BEGIN;

UPDATE email_attachment a SET status = 'pending', last_attempt_at = NULL,
  detail = jsonb_build_object('reason', 'reading the DP charges page', 'retried_after', 'imported')
FROM email_message m
WHERE m.raw_event_id = a.raw_event_id AND m.header_from ILIKE '%groww%'
  AND a.status = 'imported' AND a.detail->>'document' = 'contract_note';

DO $$
DECLARE
  funds BIGINT;
  owner BIGINT;
  acc BIGINT;
  other BIGINT;
  e BIGINT;
  r RECORD;
BEGIN
  SELECT id, owner_member_id INTO funds, owner FROM account
  WHERE household_id = 1 AND name = 'Assets:Broker:GROWW-INVEST-TECH-PRIVATE-LIMITED:2063:Funds';
  IF funds IS NULL OR owner IS NULL
     OR NOT EXISTS (SELECT 1 FROM account WHERE household_id = 1 AND name = 'Expenses:Investments:Kairav:STT' AND owner_member_id = owner)
     OR EXISTS (SELECT 1 FROM journal_entry WHERE household_id = 1 AND narration LIKE 'Groww funds ledger:%') THEN
    RETURN;
  END IF;

  SELECT id INTO acc FROM account WHERE household_id = 1 AND name = 'Expenses:Investments:Kairav:DP-Charges';
  IF acc IS NULL THEN
    INSERT INTO account (household_id, name, kind, owner_member_id)
    VALUES (1, 'Expenses:Investments:Kairav:DP-Charges', 'expense', owner) RETURNING id INTO acc;
  END IF;
  SELECT id INTO other FROM account WHERE household_id = 1 AND name = 'Expenses:Investments:Kairav:Other-Charges';
  IF other IS NULL THEN
    INSERT INTO account (household_id, name, kind, owner_member_id)
    VALUES (1, 'Expenses:Investments:Kairav:Other-Charges', 'expense', owner) RETURNING id INTO other;
  END IF;

  FOR r IN SELECT * FROM (VALUES
      (DATE '2026-06-01', 'Groww funds ledger: rounding on the 1 Jun settlement', 'other', -3),
      (DATE '2026-08-21', 'Groww funds ledger: DDPI charges', 'dp', 11800)
    ) AS v(day, narr, kind, paise)
  LOOP
    e := nextval(pg_get_serial_sequence('journal_entry', 'id'));
    INSERT INTO journal_entry (id, household_id, entry_date, narration, created_by)
    VALUES (e, 1, r.day, r.narr, 'system');
    INSERT INTO posting (entry_id, account_id, amount_paise) VALUES
      (e, CASE r.kind WHEN 'dp' THEN acc ELSE other END, r.paise),
      (e, funds, -r.paise);
  END LOOP;
END $$;

COMMIT;
