-- Opening locked statements without typing a password each month (Kairav 2026-12-15).
--
-- 1. Bank customer IDs (HDFC locks its account statements with the Customer ID) ride inside the
--    sealed member_secret identity; no schema change for them.
-- 2. account_holder: people whose statements reach the family but who don't use the app (Nitin HUF,
--    a grandparent). The admin keeps their name and statement details, sealed with AES-256-GCM
--    under SECRETS_KEY (additional data "account_holder:<household>:<id>"), like member_secret.
-- 3. statement_password: a password a member typed into a locked statement's card and chose to
--    remember, kept per member and sender address (and the account, once the statement matched
--    one), sealed under SECRETS_KEY (additional data
--    "statement_password:<household>:<member>:<sender>"). Never stored unless the member asked.
--
-- Only the owner role (the backend's system pool) reads either table: money_app has no grant and
-- row-level security is on with no policy, as for member_secret.

CREATE TABLE account_holder (
  id                    BIGSERIAL PRIMARY KEY,
  household_id          BIGINT NOT NULL REFERENCES household(id),
  name                  TEXT NOT NULL CHECK (name <> ''),
  sealed                BYTEA NOT NULL,
  updated_by_member_id  BIGINT REFERENCES member(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX account_holder_name_idx ON account_holder (household_id, lower(name));
ALTER TABLE account_holder ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON account_holder FROM money_app;

CREATE TABLE statement_password (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  sender        TEXT NOT NULL CHECK (sender <> ''),     -- the From address, lower case
  registry_id   BIGINT REFERENCES account_registry(id) ON DELETE SET NULL,
  sealed        BYTEA NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX statement_password_key_idx ON statement_password (member_id, sender, (COALESCE(registry_id, 0)));
CREATE INDEX statement_password_sender_idx ON statement_password (household_id, sender);
ALTER TABLE statement_password ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON statement_password FROM money_app;
