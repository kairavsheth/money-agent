-- 300_entry_lines.sql: where a transaction's money sits now, read in one place.
--
-- The books are append-only, so an edit never changes an entry: re-filing a payment posts a
-- category move (same raw event), a Splitwise change reverses the old version, a match posts a
-- reclass. Code that read only the first entry's postings saw the category a payment was first
-- filed under (a payment moved to Expenses:Health:Medical later was never offered as a claim; one
-- moved to a loan still counted as pocket-money spending).
--
-- entry_lines(entry) nets every entry of the transaction: the entry, the entries made from the
-- same raw event (category moves), and the entries reversing any of them (reversals before this
-- migration carry no raw event; ledger.Reverse now copies the original's raw event and date). Lines
-- that net to nothing are left out, so a fully reversed transaction has none. It runs with the
-- caller's rights: row-level security applies as for any read.
--
-- Use it for "what is this payment's category / spend now". Totals over a period still sum
-- postings by entry_date: every move and reversal is dated on the original's date.

BEGIN;

CREATE FUNCTION entry_lines(p_entry BIGINT) RETURNS TABLE (account_id BIGINT, amount_paise BIGINT)
LANGUAGE sql STABLE AS $$
  WITH h AS (SELECT id, household_id, raw_event_id FROM journal_entry WHERE id = p_entry),
  g AS (
    SELECT e.id FROM journal_entry e JOIN h ON e.id = h.id
      OR (h.raw_event_id IS NOT NULL AND e.household_id = h.household_id AND e.raw_event_id = h.raw_event_id)),
  t AS (SELECT id FROM g UNION SELECT r.id FROM journal_entry r WHERE r.reverses_id IN (SELECT id FROM g))
  SELECT p.account_id, sum(p.amount_paise)::bigint
  FROM t JOIN posting p ON p.entry_id = t.id
  GROUP BY p.account_id HAVING sum(p.amount_paise) <> 0
$$;

COMMIT;
