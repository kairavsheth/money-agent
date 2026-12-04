-- 041_splitwise_composio.sql: every member links their own Splitwise through Composio's managed OAuth.
--  * provider: 'env' (the key or gateway named by token_env, as before) or 'composio' (the deployment's
--    COMPOSIO_API_KEY plus this member's connected account)
--  * composio_user_id: the Composio user we created the link for (money-<household>-<member>)
--  * composio_account_id: the connected account sync reads through; pending_account_id: a link the
--    member hasn't finished in the browser yet (a re-link keeps syncing the old account meanwhile)
--  * status: pending (never linked yet), active, expired (Composio lost the grant: link again),
--    revoked (unlinked). Synced data stays whatever the status.
--  No token is ever stored: Composio holds the OAuth grant.

BEGIN;

ALTER TABLE splitwise_connection
  ALTER COLUMN splitwise_user_id DROP NOT NULL,
  ALTER COLUMN token_env DROP NOT NULL,
  ADD COLUMN provider            TEXT NOT NULL DEFAULT 'env' CHECK (provider IN ('env','composio')),
  ADD COLUMN status              TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('pending','active','expired','revoked')),
  ADD COLUMN status_reason       TEXT,
  ADD COLUMN composio_user_id    TEXT,
  ADD COLUMN composio_account_id TEXT,
  ADD COLUMN pending_account_id  TEXT,
  ADD COLUMN splitwise_user_name TEXT,
  ADD COLUMN linked_at           TIMESTAMPTZ,
  ADD COLUMN unlinked_at         TIMESTAMPTZ;

UPDATE splitwise_connection SET linked_at = created_at;

ALTER TABLE splitwise_connection
  ADD CONSTRAINT splitwise_connection_env_check CHECK (provider <> 'env' OR status <> 'active' OR token_env IS NOT NULL),
  ADD CONSTRAINT splitwise_connection_composio_check
    CHECK (provider <> 'composio' OR status <> 'active' OR composio_account_id IS NOT NULL),
  ADD CONSTRAINT splitwise_connection_user_check CHECK (status <> 'active' OR splitwise_user_id IS NOT NULL);

CREATE UNIQUE INDEX splitwise_connection_pending ON splitwise_connection (pending_account_id) WHERE pending_account_id IS NOT NULL;

-- Inbox kind: a member's Splitwise link stopped working and they have to link it again.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  -- The constraint may read kind IN (...), ARRAY['a'::text, ...] or '{a,b}'::text[]: take every word
  -- that isn't SQL.
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['splitwise_relink'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  -- Written back as a quoted IN list, the form every other migration can read.
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
