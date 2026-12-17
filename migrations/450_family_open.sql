-- 450_family_open.sql: anyone in the family may open any family payment; only their own screens
-- stay scoped to them.
--
-- Kairav (2026-12-16): "we don't really have walls or boundaries preventing us from looking into
-- each others activities - we are open that way. we just don't want to be loaded with each others
-- clutter on our apps." He tapped Open on "Transfer to HDFC ··5774" (the other side of his ··1492
-- payment to Dad's card) and got a 404: the matched link was found by the system, but the page is
-- read as the member and can_see_entry hid Dad's card side from him.
--
-- can_see_entry stays as it is: History, Home, the cards, analytics and Ask lean on it to mean
-- "mine" (it is what keeps others' clutter off them). Instead a request may set app.open_family:
-- the payment page and its sources (read only), and History's Family view, set it. These SELECT
-- policies are permissive, so they widen what that one transaction reads and nothing else. Writes
-- keep their own policies, so another member's payment can be looked at, not changed.

BEGIN;

CREATE OR REPLACE FUNCTION app_open_family() RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
  SELECT COALESCE(current_setting('app.open_family', true), '') = 'on'
$$;
GRANT EXECUTE ON FUNCTION app_open_family() TO money_app;

DO $$
DECLARE t TEXT;
BEGIN
  FOREACH t IN ARRAY ARRAY['journal_entry','posting','txn_attribution','account','account_registry','raw_event',
      'raw_event_entry','txn_context','txn_context_excluded','household_transfer','splitwise_match','txn_comment',
      'not_transfer','card_payment','txn_proposal'] LOOP
    EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_open_family', t);
    IF t IN ('posting','txn_context','txn_context_excluded') THEN
      -- No household_id of their own; the entry decides.
      EXECUTE format('CREATE POLICY %I ON %I FOR SELECT USING (app_open_family() AND EXISTS (
        SELECT 1 FROM journal_entry e WHERE e.id = %I.entry_id AND e.household_id = app_household()))', t || '_open_family', t, t);
    ELSE
      EXECUTE format('CREATE POLICY %I ON %I FOR SELECT USING (app_open_family() AND household_id = app_household())', t || '_open_family', t);
    END IF;
  END LOOP;
END $$;

COMMIT;
