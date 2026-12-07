-- 070_account_edit.sql: accounts the household can manage from the phone.
--
-- nickname is what people call an account ("Dad's salary account"); verified_at is set when the
-- owner confirms an account that was registered from a message; archived_at hides an account that
-- isn't the household's (its new payments are ignored, its ledger history stays).

BEGIN;

ALTER TABLE account_registry
  ADD COLUMN nickname    TEXT CHECK (nickname IS NULL OR length(nickname) <= 60),
  ADD COLUMN verified_at TIMESTAMPTZ,
  ADD COLUMN archived_at TIMESTAMPTZ;

-- Accounts added by hand were checked by whoever added them.
UPDATE account_registry r SET verified_at = r.created_at
 WHERE NOT EXISTS (SELECT 1 FROM inbox_item i WHERE i.kind = 'registry_prompt'
                   AND i.household_id = r.household_id AND (i.payload->>'registry_id')::bigint = r.id);

COMMIT;
