-- 440_followup_entry_visibility.sql: a follow-up entry is only as visible as the payment it belongs to.
--
-- Kairav (2026-12-16) saw "Not a transfer: ADANI DIGITAL LABS PRI" on a ₹2 payment of Prachi's own
-- card. The card payment itself was hidden from him (her card is private), but the entry that undid
-- its wrong transfer pairing moved money between two shared accounts (clearing and Uncategorized),
-- so can_see_entry let everyone see it, and History headed the row with that entry's narration.
-- The same held for any later entry on a private payment that posts only to shared accounts (a
-- category move, a transfer clearing line).
--
-- Now an entry with no restricted posting of its own is hidden when a related entry (same raw
-- event, or the entry it reverses) posts to a restricted account the member may not see and the
-- payment isn't attributed to them. Entries with a restricted posting, and attribution, decide as
-- before.

CREATE OR REPLACE FUNCTION can_see_entry(p_id BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (SELECT 1 FROM journal_entry e WHERE e.id = p_id AND e.household_id = app_household())
     AND (
       EXISTS (SELECT 1 FROM txn_attribution t WHERE t.entry_id = p_id
               AND app_member() IN (t.spent_by_member_id, t.spent_for_member_id))
       OR EXISTS (SELECT 1 FROM posting p WHERE p.entry_id = p_id
                  AND account_restricted(p.account_id) AND can_see_account(p.account_id))
       OR (NOT EXISTS (SELECT 1 FROM posting p WHERE p.entry_id = p_id AND account_restricted(p.account_id))
           AND NOT EXISTS (
             SELECT 1 FROM journal_entry e JOIN journal_entry o ON o.id <> e.id AND o.household_id = e.household_id
               AND ((e.raw_event_id IS NOT NULL AND o.raw_event_id = e.raw_event_id) OR o.id = e.reverses_id)
             WHERE e.id = p_id
               AND EXISTS (SELECT 1 FROM posting p WHERE p.entry_id = o.id AND account_restricted(p.account_id))
               AND NOT EXISTS (SELECT 1 FROM posting p WHERE p.entry_id = o.id
                               AND account_restricted(p.account_id) AND can_see_account(p.account_id))
               AND NOT EXISTS (SELECT 1 FROM txn_attribution t WHERE t.entry_id = o.id
                               AND app_member() IN (t.spent_by_member_id, t.spent_for_member_id)))))
$$;
