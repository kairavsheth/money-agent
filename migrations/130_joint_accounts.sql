-- 130_joint_accounts.sql: joint accounts, with a primary holder and a manager.
--
-- Kairav (2026-12-08): many family accounts are held jointly, so every holder's phone and mailbox
-- gets the same alert. The payment is kept once (capture's duplicate check, now serialised so two
-- phones syncing at once can't both add it), booked under the primary holder
-- (account_registry.legal_owner_member_id), and its questions go to whoever manages the account
-- (account_access role 'manager'; the primary holder when nobody is named). Joint holders are
-- account_access role 'user'.
--
-- A payment that hasn't been filed yet follows the same rule as a filed one (spec invariant 11):
-- the people who hold, manage or use the account it was paid from can see it. Read only: answers
-- still go through the API's checks on the owner role.

BEGIN;

CREATE POLICY txn_proposal_account ON txn_proposal FOR SELECT USING (
  household_id = app_household() AND registry_id IS NOT NULL AND can_see_registry(registry_id));

-- The primary holder needs no other role on their own account (older edits could leave one).
DELETE FROM account_access x USING account_registry r
 WHERE x.registry_id = r.id AND x.member_id = r.legal_owner_member_id;

COMMIT;
