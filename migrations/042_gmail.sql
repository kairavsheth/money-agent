-- 042_gmail.sql: email arrives through the Gmail API, not forwarding.
--
-- Anyone in the household signs in with Google from the app (read-only Gmail scope) for each
-- mailbox the household wants read: personal @gmail.com accounts, Workspace accounts, a family
-- account that carries one alias per member, shared subscription mailboxes. A mailbox is its own
-- thing, not one member's:
--  * member_id is who its mail belongs to by default; NULL with shared = true means the household's
--  * gmail_alias maps an address the mailbox receives (To / Delivered-To) to a member, so a family
--    account with kairav.bank@ and dad.bank@ aliases splits its mail between them
-- The refresh token is sealed with SECRETS_KEY and never leaves the owner role. /tick reads each
-- mailbox incrementally (Gmail history) and triages every new message on its sender and subject
-- alone: only money mail (bank alerts, statements, orders, bookings, bills, subscriptions, refunds)
-- is fetched in full and goes through the email intake as before. Everything else is skipped and
-- nothing about it is kept.
--
-- The Cloudflare Email Worker and its recipient routes (email_route) are gone.

BEGIN;

DROP TABLE email_route;

-- One linked mailbox.
--  * status: active, expired (Google refused the grant: sign in again), revoked (removed)
--  * refresh_token_sealed: AES-256-GCM under SECRETS_KEY, bound to this row's id
--  * history_id: Gmail's cursor; mail after it is read on the next sync
--  * queue: Gmail message ids found but not triaged yet (ids only, no content)
--  * backfill_page: the next page of the first look back (backfill_after onwards)
CREATE TABLE gmail_connection (
  id                    BIGSERIAL PRIMARY KEY,
  household_id          BIGINT NOT NULL REFERENCES household(id),
  address               TEXT NOT NULL CHECK (address = lower(address) AND address LIKE '%_@_%'),
  label                 TEXT NOT NULL DEFAULT '',
  member_id             BIGINT REFERENCES member(id),
  shared                BOOLEAN NOT NULL DEFAULT false,
  linked_by             BIGINT NOT NULL REFERENCES member(id),
  status                TEXT NOT NULL CHECK (status IN ('active','expired','revoked')),
  status_reason         TEXT,
  refresh_token_sealed  BYTEA,
  history_id            TEXT,
  queue                 TEXT[] NOT NULL DEFAULT '{}',
  backfill_after        TIMESTAMPTZ,
  backfill_page         TEXT,
  backfill_done         BOOLEAN NOT NULL DEFAULT false,
  linked_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_synced_at        TIMESTAMPTZ,
  unlinked_at           TIMESTAMPTZ,
  UNIQUE (household_id, address),
  CHECK (status <> 'active' OR refresh_token_sealed IS NOT NULL),
  CHECK (shared OR member_id IS NOT NULL)
);

-- Addresses a mailbox receives for particular members (aliases, plus-addresses, group addresses).
CREATE TABLE gmail_alias (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  connection_id  BIGINT NOT NULL REFERENCES gmail_connection(id),
  address        TEXT NOT NULL CHECK (address = lower(address) AND address LIKE '%_@_%'),
  member_id      BIGINT NOT NULL REFERENCES member(id),
  UNIQUE (connection_id, address)
);

-- A sign-in someone started and hasn't finished. Only the hash of the OAuth state is kept, with
-- what the new mailbox should look like once it is linked.
CREATE TABLE gmail_link_state (
  state_sha256  TEXT PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),     -- who is signing in
  owner_id      BIGINT REFERENCES member(id),              -- whose mail it is by default
  shared        BOOLEAN NOT NULL DEFAULT false,
  label         TEXT NOT NULL DEFAULT '',
  expires_at    TIMESTAMPTZ NOT NULL
);

-- Senders the household always or never wants read. pattern is an address or a domain (which also
-- covers its subdomains).
CREATE TABLE email_sender_rule (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  pattern       TEXT NOT NULL CHECK (pattern = lower(pattern) AND pattern <> ''),
  action        TEXT NOT NULL CHECK (action IN ('always','never')),
  created_by    BIGINT REFERENCES member(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, pattern)
);

-- Which Gmail message an email came from (NULL for mail that came through the old Worker), and
-- whether it is the household's (a shared mailbox, no member's alias) rather than member_id's alone.
ALTER TABLE email_message ADD COLUMN gmail_connection_id BIGINT REFERENCES gmail_connection(id),
  ADD COLUMN gmail_id TEXT,
  ADD COLUMN household_shared BOOLEAN NOT NULL DEFAULT false;
CREATE UNIQUE INDEX email_message_gmail_idx ON email_message (gmail_connection_id, gmail_id) WHERE gmail_id IS NOT NULL;

-- Inbox kind: a mailbox stopped syncing and someone has to sign in with Google again.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['gmail_relink'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

-- Row-level security. Mailboxes, aliases and sender rules are the household's to see (never the
-- sealed token: no column grant). Household-shared email is visible to every member; the rest stays
-- with its member. Writes come from the owner role.
ALTER TABLE gmail_connection ENABLE ROW LEVEL SECURITY;
CREATE POLICY gmail_connection_household ON gmail_connection FOR SELECT
  USING (household_id = app_household());
GRANT SELECT (id, household_id, address, label, member_id, shared, linked_by, status, status_reason,
  linked_at, last_synced_at, unlinked_at) ON gmail_connection TO money_app;

ALTER TABLE gmail_alias ENABLE ROW LEVEL SECURITY;
CREATE POLICY gmail_alias_household ON gmail_alias FOR SELECT USING (household_id = app_household());
GRANT SELECT ON gmail_alias TO money_app;

ALTER TABLE gmail_link_state ENABLE ROW LEVEL SECURITY;

ALTER TABLE email_sender_rule ENABLE ROW LEVEL SECURITY;
CREATE POLICY email_sender_rule_household ON email_sender_rule FOR SELECT
  USING (household_id = app_household());
GRANT SELECT ON email_sender_rule TO money_app;

CREATE POLICY email_message_household_shared ON email_message FOR SELECT
  USING (household_id = app_household() AND household_shared);

COMMIT;
