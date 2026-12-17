-- 500_groww_charges.sql: Groww's funds ledger (Kairav uploaded it 2026-12-17) shows charges that are
-- on no contract note: DP charges taken from sell proceeds (21 Aug ₹47.20, 28 Oct ₹23.60, 4 Dec
-- ₹47.20), the DDPI fee (21 Aug ₹118) and 3 paise of rounding on the 1 Jun buy. They are the whole
-- ₹235.97 gap on the Groww 2063 funds card. Kairav chose to book these once ("Just book these
-- four now"). Prod household 1 only; does nothing anywhere else or if already booked.
BEGIN;

DO $$
DECLARE
  funds BIGINT;
  owner BIGINT;
  dp BIGINT;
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

  SELECT id INTO dp FROM account WHERE household_id = 1 AND name = 'Expenses:Investments:Kairav:DP-Charges';
  IF dp IS NULL THEN
    INSERT INTO account (household_id, name, kind, owner_member_id)
    VALUES (1, 'Expenses:Investments:Kairav:DP-Charges', 'expense', owner) RETURNING id INTO dp;
  END IF;
  SELECT id INTO other FROM account WHERE household_id = 1 AND name = 'Expenses:Investments:Kairav:Other-Charges';
  IF other IS NULL THEN
    INSERT INTO account (household_id, name, kind, owner_member_id)
    VALUES (1, 'Expenses:Investments:Kairav:Other-Charges', 'expense', owner) RETURNING id INTO other;
  END IF;

  FOR r IN SELECT * FROM (VALUES
      (DATE '2026-06-01', 'Groww funds ledger: rounding on the 1 Jun settlement', 'other', -3),
      (DATE '2026-08-21', 'Groww funds ledger: DP charges on the 21 Aug sell', 'dp', 4720),
      (DATE '2026-08-21', 'Groww funds ledger: DDPI charges', 'dp', 11800),
      (DATE '2026-10-28', 'Groww funds ledger: DP charges on the 28 Oct sell', 'dp', 2360),
      (DATE '2026-12-04', 'Groww funds ledger: DP charges on the 4 Dec sell', 'dp', 4720)
    ) AS v(day, narr, acc, paise)
  LOOP
    e := nextval(pg_get_serial_sequence('journal_entry', 'id'));
    INSERT INTO journal_entry (id, household_id, entry_date, narration, created_by)
    VALUES (e, 1, r.day, r.narr, 'system');
    INSERT INTO posting (entry_id, account_id, amount_paise) VALUES
      (e, CASE r.acc WHEN 'dp' THEN dp ELSE other END, r.paise),
      (e, funds, -r.paise);
  END LOOP;
END $$;

COMMIT;
